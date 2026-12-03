#!/usr/bin/env bash
# Run golangci-lint over one Go module, reporting only issues the change
# introduces (--new-from-rev against the comparison base).
#
# server.yml, cli.yml and ci.yml all carried a copy of this block: resolve the
# push `before` / the PR base, fail closed when the base does not resolve, skip
# the null-`before` push case (there is no "new" there), then run
# `golangci-lint run --allow-parallel-runners --new-from-rev="$BASE" ./...`.
# Three copies of a fail-closed rule drift apart, and a drift here turns a red
# lint into a green one: one copy that wrongly treats an unfetchable base as
# "nothing to check" lets a finding merge as baseline debt. The block now lives
# here, and the workflows call it.
#
# Usage:
#   .github/scripts/run-golangci-new-from-rev.sh <module-dir>
#
# Run from the repository root (the workflows do; the script cds into the module
# itself, so `working-directory:` must NOT also be set on the calling step).
# <module-dir> is repo-relative, e.g. `apps/server` or `apps/cli`.
#
# Inputs, all environment variables:
#   EVENT_NAME  Event name. Defaults to $GITHUB_EVENT_NAME. `pull_request`
#               selects PR mode; anything else (push, workflow_call,
#               workflow_dispatch) is push mode.
#   BASE_REF    PR base branch. Defaults to $GITHUB_BASE_REF.
#   BEFORE      Push `before` commit, i.e. `${{ github.event.before }}`. Empty
#               on workflow_dispatch/workflow_call and the null SHA on a
#               ref-creating push.
#
# Everything else (GOWORK, GOLANGCI_LINT_CACHE, the golangci-lint binary on
# PATH) is the caller's: server.yml sets GOWORK job-wide, cli.yml and ci.yml set
# it per step, and every caller uses a per-job GOLANGCI_LINT_CACHE. This script
# deliberately does not set any of them, so the PR-local run and the promotion
# keep sharing one toolchain configuration.

set -euo pipefail

if [ "$#" -ne 1 ] || [ -z "${1:-}" ]; then
  echo "usage: $0 <module-dir>" >&2
  exit 2
fi

module_dir=$1
if [ ! -d "$module_dir" ]; then
  echo "ERROR: module directory '$module_dir' does not exist (run from the repo root)" >&2
  exit 2
fi

event_name=${EVENT_NAME:-${GITHUB_EVENT_NAME:-}}

if [ "$event_name" = pull_request ]; then
  base_ref=${BASE_REF:-${GITHUB_BASE_REF:-}}
  if [ -z "$base_ref" ]; then
    # A PR always has a base ref; an empty one means the calling step lost it.
    # Erroring is safer than resolving `origin/` (or worse, skipping): a
    # silently skipped ratchet is exactly how a finding becomes baseline debt.
    echo "::error::pull_request run has no base ref (BASE_REF/GITHUB_BASE_REF is empty)" >&2
    exit 1
  fi
  # Best effort, as before: the checkout is `fetch-depth: 0`, so `origin/<base>`
  # usually already exists; a re-fetch keeps a shallow or stale checkout honest.
  git fetch --no-tags --prune origin \
    "+refs/heads/${base_ref}:refs/remotes/origin/${base_ref}" 2>/dev/null || true
  base="origin/${base_ref}"
else
  base=${BEFORE:-}
fi

# A push that creates a ref has no `before` commit -- GitHub sends the null SHA
# -- and workflow_dispatch/workflow_call have none at all, so "new issues" has
# no meaning there: every pre-existing finding would be counted and the ratchet
# would fail on debt it exists to preserve. Skip only that case. The next push
# uses this commit as its base, so the baseline is kept, not reset.
#
# Any *other* unresolvable base is an error, not a skip: on a PR the base is
# `origin/${GITHUB_BASE_REF}`, which exists only because of the fetch above --
# treating a failed fetch as "no base" would turn a red lint into a green one.
case "$base" in
  "" | 0000000000000000000000000000000000000000)
    echo "::warning::no base commit (ref created by this push) — skipping the new-issues ratchet"
    exit 0
    ;;
esac
if ! git rev-parse --verify --quiet "${base}^{commit}" >/dev/null; then
  echo "::error::base '${base}' does not resolve, so the new-issues ratchet cannot run" >&2
  exit 1
fi

cd "$module_dir"

# `--allow-parallel-runners` drops golangci-lint's lock file. It is
# `os.TempDir()/golangci-lint.lock` -- /tmp, which concurrent jobs on one host
# share, and GOLANGCI_LINT_CACHE does not move it. Safe here because every
# caller uses a per-job cache: the lock protects a cache nothing else writes.
golangci-lint run --allow-parallel-runners --new-from-rev="$base" ./...
