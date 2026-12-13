#!/usr/bin/env bash
# lint-swift.sh — SwiftFormat + SwiftLint coverage for the Mac connector.
#
# Scope is a *ratchet*: only the files passed as arguments, or (when none are
# passed) the Swift files changed on this branch relative to BASE (default:
# origin/main), are checked — always constrained to apps/connector.mac so an
# unrelated tree (e.g. apps/ios) is never linted with the connector's config.
# The ratchet mirrors golangci-lint's `--new-from-rev` usage elsewhere in this
# repo (`lefthook.yml`) and keeps *new* drift out.
#
# Hard scope: every candidate path is canonicalised (symlinks and `..`
# resolved) and the RESOLVED path must live under the resolved
# apps/connector.mac root. Anything outside is refused with a non-zero exit
# and is never linted — a lexical prefix match alone is escapable because `*`
# crosses `/` (e.g. `apps/ios/../connector.mac/...`).
#
# Missing tooling FAILS CLOSED. A skip-and-exit-0 used to let the lefthook
# `connector-mac-swift` hook report success without linting anything, because
# the baseline is count-sensitive: touching any baselined file invalidates its
# entry, and that regression then reached `dev` unseen (#925). When
# swiftformat/swiftlint are not on PATH this script exits non-zero with install
# instructions. The only opt-out is an explicit LINT_SWIFT_SKIP=1 on a local
# host, which prints a loud warning; CI refuses it, so the ratchet always runs
# where a merge is gated.
#
# SwiftFormat debt is fully paid down — the whole tree is format-clean, so any
# touched file must stay clean. SwiftLint still carries a small set of
# structural violations (long files/types/functions, high cyclomatic
# complexity) that need refactors, not formatting; those are recorded in
# `.swiftlint.baseline` and ignored, so only NEW violations fail. Lower that
# baseline as the remaining debt is refactored — never raise it. Regenerate it
# (from the repo root) after an intentional change to the remaining debt:
#   swiftlint lint --write-baseline apps/connector.mac/.swiftlint.baseline \
#     --config apps/connector.mac/.swiftlint.yml apps/connector.mac
#
# Usage:
#   Scripts/lint-swift.sh [file ...]      # lint the given Swift files
#   BASE=<ref> Scripts/lint-swift.sh      # lint files changed since <ref>
#   LINT_SWIFT_SKIP=1 Scripts/lint-swift.sh  # local-only opt-out (loud; CI refuses)
set -euo pipefail

repo_root="$(cd "$(git rev-parse --show-toplevel)" && pwd -P)"
cd "$repo_root"

connector_dir="apps/connector.mac"
# Resolved scope root — the single source of truth for the scope decision.
connector_root="$(cd "${connector_dir}" && pwd -P)"

# Canonicalise a candidate path to an absolute, symlink-resolved form. Rejects
# `..`/`.` components outright, then resolves with `realpath -m` when available
# (GNU / modern BSD), falling back to resolving the parent directory with
# `cd` + `pwd -P`. Prints the resolved path on success; non-zero when the path
# cannot be resolved. Callers must make the scope decision on this output.
canonical_path() {
  local path="$1" resolved dir base
  case "/${path}/" in
    *"/../"* | *"/./"*) return 1 ;;
  esac
  if command -v realpath >/dev/null 2>&1 && resolved="$(realpath -m "${path}" 2>/dev/null)"; then
    printf '%s\n' "${resolved}"
    return 0
  fi
  dir="$(dirname "${path}")"
  base="$(basename "${path}")"
  if resolved="$(cd "${dir}" 2>/dev/null && pwd -P)"; then
    printf '%s/%s\n' "${resolved}" "${base}"
    return 0
  fi
  return 1
}

# Is this a CI run? Any GitHub Actions run counts (GITHUB_ACTIONS is always set
# there), and so does a truthy CI. Local shells that export CI=false/0/no do
# not. Used only to refuse the explicit skip opt-out — CI must never skip.
is_ci() {
  if [ -n "${GITHUB_ACTIONS:-}" ]; then
    return 0
  fi
  case "${CI:-}" in
    '' | 0 | false | FALSE | False | no | NO) return 1 ;;
    *) return 0 ;;
  esac
}

missing_tools=()
command -v swiftformat >/dev/null 2>&1 || missing_tools+=(swiftformat)
command -v swiftlint >/dev/null 2>&1 || missing_tools+=(swiftlint)

if [ "${#missing_tools[@]}" -ne 0 ]; then
  {
    echo "lint-swift: missing Mac connector lint tool(s): ${missing_tools[*]}"
    echo "lint-swift: the ratchet cannot run, so this is NOT a clean result."
    echo "lint-swift: install them:"
    echo "lint-swift:   macOS (Homebrew): brew install swiftformat swiftlint"
    echo "lint-swift:   Linux (CI assets), from .github/workflows/connector.yml:"
    echo "lint-swift:     swiftformat_linux.zip        -> install as 'swiftformat'"
    echo "lint-swift:     swiftlint_linux_amd64.zip    -> install 'swiftlint-static' as 'swiftlint'"
    echo "lint-swift:   the pinned versions are connector.yml's SWIFTFORMAT_VERSION"
    echo "lint-swift:   and SWIFTLINT_VERSION."
  } >&2

  if [ -n "${LINT_SWIFT_SKIP:-}" ]; then
    if [ "${LINT_SWIFT_SKIP}" != "1" ]; then
      echo "lint-swift: LINT_SWIFT_SKIP=${LINT_SWIFT_SKIP} is not a recognised opt-out; use LINT_SWIFT_SKIP=1." >&2
      exit 1
    fi
    if is_ci; then
      echo "lint-swift: LINT_SWIFT_SKIP=1 is refused in CI — the ratchet must run here." >&2
      exit 1
    fi
    {
      echo "lint-swift: WARNING: LINT_SWIFT_SKIP=1 — SKIPPING Mac connector lint."
      echo "lint-swift: WARNING: nothing was linted; this is a deliberate local opt-out."
      echo "lint-swift: WARNING: CI refuses this opt-out, so drift is still caught before merge."
    } >&2
    exit 0
  fi

  echo "lint-swift: failing closed (set LINT_SWIFT_SKIP=1 to skip on a local host)." >&2
  exit 1
fi

# Swift pathspecs, scoped to the connector tree. `**/*.swift` covers nested
# files and `*.swift` the files directly under the connector root; both are
# listed so neither shape is missed (`**` also matches zero directories, but
# being explicit is version-proof).
swift_pathspecs=(
  "${connector_dir}/**/*.swift"
  "${connector_dir}/*.swift"
)

if [ "$#" -gt 0 ]; then
  candidates=("$@")
else
  base="${BASE:-origin/main}"
  # An unset/zero BASE (e.g. a brand-new branch push) is not a usable commit;
  # fall back to origin/main before giving up.
  if ! git rev-parse -q --verify "${base}^{commit}" >/dev/null 2>&1; then
    echo "lint-swift: BASE '$base' is not a known commit, falling back to origin/main"
    base="origin/main"
  fi
  if ! git rev-parse -q --verify "${base}^{commit}" >/dev/null 2>&1; then
    echo "lint-swift: no usable BASE ref, skipping"
    exit 0
  fi
  mapfile -t candidates < <(git diff --name-only --diff-filter=ACMR "${base}...HEAD" -- "${swift_pathspecs[@]}" || true)
fi

# Scope is decided on the CANONICAL path (symlinks + `..` resolved), never the
# raw string: a lexical `case` prefix match is escapable because `*` crosses
# `/`. Anything resolving outside the connector root is refused (fail closed)
# and never linted. Applies to explicit args AND `{staged_files}`/BASE alike.
# Dedup: lefthook may hand the same file once per matching glob pattern, and
# different spellings can resolve to one file.
swift_files=()
declare -A seen=()
refused=0
for f in "${candidates[@]}"; do
  f="${f#./}"
  if ! abs="$(canonical_path "$f")"; then
    echo "lint-swift: REFUSED (unresolvable/unsafe path): ${f}" >&2
    refused=1
    continue
  fi
  case "$abs" in
    "${connector_root}"/*.swift) ;;
    *)
      echo "lint-swift: REFUSED (outside ${connector_dir}): ${f}" >&2
      refused=1
      continue
      ;;
  esac
  [ -f "$abs" ] || continue
  # Lint with a repo-root-relative path so SwiftLint's --baseline (whose
  # entries are repo-root-relative) keeps matching.
  rel="${abs#"${repo_root}/"}"
  [ -n "${seen[$rel]:-}" ] && continue
  seen[$rel]=1
  swift_files+=("$rel")
done

if [ "$refused" -ne 0 ]; then
  echo "lint-swift: refusing to continue with out-of-scope arguments" >&2
  exit 2
fi

if [ "${#swift_files[@]}" -eq 0 ]; then
  echo "lint-swift: no Swift files to check"
  exit 0
fi

echo "lint-swift: checking ${#swift_files[@]} file(s)"
printf '  %s\n' "${swift_files[@]}"

echo "— swiftformat --lint"
# Retry a CRASHED swiftformat (exit 139, SIGSEGV) but never a real finding
# (exit 1); shared with apps/ios/Scripts/lint-swift.sh — see
# scripts/lib/swiftformat-lint.sh.
# shellcheck source=../../scripts/lib/swiftformat-lint.sh
# shellcheck disable=SC1091
. "${repo_root}/scripts/lib/swiftformat-lint.sh"
swiftformat_lint_retry_on_crash "${connector_dir}/.swiftformat" "${swift_files[@]}"

echo "— swiftlint"
# Same exposure as the iOS ratchet: SwiftLint exits 70 when one of its own rules
# times out on a contended runner. Retry only that signature; a real violation
# or an internal error still fails — see scripts/lib/swiftlint-lint.sh (#1779).
# shellcheck source=../../scripts/lib/swiftlint-lint.sh
# shellcheck disable=SC1091
. "${repo_root}/scripts/lib/swiftlint-lint.sh"
swiftlint_lint_retry_on_timeout \
  "${connector_dir}/.swiftlint.yml" \
  "${connector_dir}/.swiftlint.baseline" \
  "${swift_files[@]}"
