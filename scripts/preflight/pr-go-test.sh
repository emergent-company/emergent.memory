#!/usr/bin/env bash
# Guard: run the apps/server unit tests of the packages a PR touches (#1860).
#
# WHY. `server / Unit Tests` (server.yml) has no `pull_request` trigger: feature
# PRs go to `dev` for a fast lane and the suite runs on the `dev -> main`
# promotion and on pushes to `main`. So a branch that breaks a unit test merges
# green and the breakage surfaces at the cut. Measured over the 40 most recent
# `promotion.yml` runs as of 2026-12-03 (10 failed, 8 of them lint), two of the
# ten were a `server / Unit Tests` failure:
#
#   * a real assertion failure, `--- FAIL: TestRouteRequiredScopesAreMintable`,
#     on a `dev` whose every PR check had been green (#1860);
#   * `panic: test timed out after 10m0s` in `domain/catalog`.
#
# Running the whole suite on every PR is not the answer: it takes ~16 minutes on
# the seven-slot `memory` pool, which is the reason the heavy suites are off
# feature PRs in the first place. The cheap half is package-scoped: the required
# `ci` job already has a Go toolchain and a warm module cache (the route-authority
# guard and swagger generation compile the module above this step), so `go test`
# on the packages the PR touches is a few seconds for the common one-package PR.
# This is the same lever #1315 (`fx-graph.sh`) and #1348
# (`registry-read-predicate.sh`) took: a guard in scripts/preflight/all.sh runs
# inside the branch-protection-required `ci` job without a workflow change.
#
# WHAT IT RUNS.
#
#   1. Every apps/server Go package a changed *.go file lives in, relative to
#      the module root: `git diff --name-only <base>...HEAD -- apps/server`,
#      `dirname`, `sort -u`, then `go test -short -count=1 <pkgs>`.
#   2. The cross-cutting test packages below, whenever at least one package is
#      selected. These tests read source *outside their own package*, so a PR
#      that changes another package can break them while the changed package's
#      own tests stay green -- exactly the motivating failure, whose test lives
#      in domain/apitoken but scans every route registration under domain/. A
#      package-scoped selection alone would not have run it.
#   3. A change under apps/server that touches no *.go file is not "nothing to
#      test". go.mod/go.sum selects the whole module (`./...`): a dependency bump
#      can break any package, dependency-bump PRs are rare, and skipping would be
#      the same fail-open this guard exists to close. Any other non-Go change
#      (domain/schemas, embedded assets/fixtures) selects the pinned
#      cross-cutting packages, whose tests read exactly those inputs.
#
# `-short` matches `server / Unit Tests`: the database-backed harnesses skip
# (testdb.SkipOrFatal) instead of demanding Postgres, and domain/sandbox's
# Docker E2E tests stay behind the same flag. apps/server/tests/** is skipped
# on purpose when it is the package a change lands in: that is the DB-backed
# integration suite, it is not part of `server / Unit Tests` either, and it needs
# Postgres, which this job does not provision. Nested modules under apps/server
# (pkg/skillbundle) are skipped too; `ci` runs that module's tests in its own step.
#
# WHEN IT RUNS. The diff base is `origin/$GITHUB_BASE_REF` (the PR's target
# branch), which GitHub exports to every step automatically, so no workflow file
# has to change. The base tip is fetched before diffing (a shallow checkout does
# not have it), so the three-dot range uses the PR's current merge base; when the
# fetch fails but a local copy exists the guard says so and uses it, which can
# only over-select packages. On a push (`GITHUB_EVENT_NAME` is not `pull_request`
# or no base ref is set) there is no PR to scope to and this guard prints a skip:
# a push to `dev` still gets no unit-test run, which is the accepted gap #1860
# records alongside this change (the full suite runs on the promotion and on
# pushes to `main`).
#
# FAILS CLOSED. A PR whose base ref cannot be resolved, or whose diff cannot be
# computed, fails -- a scoped run that silently skips is the gap this guard
# exists to close. A pinned cross-cutting package that has vanished fails too,
# so the selector cannot quietly stop reaching the invariant tests it names.
#
# Env:
#   PR_GO_TEST_BASE     base revision to diff against (default: origin/${GITHUB_BASE_REF}
#                       for a pull_request event; nothing otherwise)
#   PR_GO_TEST_GO       toolchain to invoke (default `go`)
#   PR_GO_TEST_TIMEOUT  per-run `go test -timeout` (default 10m, as the unit job)
set -euo pipefail

# Test packages that read source outside their own directory, so a change to
# another apps/server package can break them. Each must stay in the list:
#   domain/apitoken         TestRouteRequiredScopesAreMintable scans every
#                           RequireAPITokenScopes literal under domain/ -- a
#                           route added anywhere can fail it (the #1860
#                           promotion failure).
#   internal/routeguard     TestExtractRealTree and
#                           TestSuperadminRoutesAreTransportGated parse the real
#                           domain/ route table. The `go run
#                           ./cmd/route-authority-guard` step in `ci` covers the
#                           extractor's production half, not these tests.
#   domain/schemaregistry   TestTheProjectTreeLockHasOneSpelling scans
#                           domain/schemas and domain/schemaregistry. (The
#                           registry liveness lint in the same package is
#                           already run by registry-read-predicate.sh.)
CROSS_CUTTING=(
  domain/apitoken
  internal/routeguard
  domain/schemaregistry
)

root="$(git rev-parse --show-toplevel)"
server_dir="$root/apps/server"
go_bin="${PR_GO_TEST_GO:-go}"
timeout="${PR_GO_TEST_TIMEOUT:-10m}"
GOWORK="${GOWORK:-off}"
export GOWORK

if [ ! -d "$server_dir" ]; then
  echo "pr-go-test: FAIL $server_dir does not exist; cannot test the server packages." >&2
  exit 1
fi

skip() {
  echo "pr-go-test: skipping ($1)"
  exit 0
}

# ---- resolve the base revision -------------------------------------------
base=""
if [ -n "${PR_GO_TEST_BASE:-}" ]; then
  base="$PR_GO_TEST_BASE"
elif [ "${GITHUB_EVENT_NAME:-}" = pull_request ] && [ -n "${GITHUB_BASE_REF:-}" ]; then
  ref="refs/remotes/origin/${GITHUB_BASE_REF}"
  # Refresh the base tip before diffing: a shallow checkout does not have the
  # base ref, and a stale one keeps the range honest only by accident. Full
  # refspec, because a bare `git fetch origin <branch>` resolves a tag of the
  # same name first and this repo publishes refs/tags/dev (#956).
  if ! git fetch --no-tags --prune origin \
    "+refs/heads/${GITHUB_BASE_REF}:${ref}" >/dev/null 2>&1; then
    if ! git rev-parse --verify --quiet "${ref}^{commit}" >/dev/null; then
      echo "pr-go-test: FAIL cannot fetch the PR base branch '${GITHUB_BASE_REF}'." >&2
      echo "  Without it the touched packages cannot be selected, so this guard" >&2
      echo "  refuses to pass on a tree it did not scope (#1860)." >&2
      exit 1
    fi
    # A stale base can only over-select packages, never under-select the PR's
    # own changes, so an unreachable origin with a local copy is not a failure.
    echo "pr-go-test: note: cannot refresh ${ref}; using the local copy (a stale base can only over-select packages)" >&2
  fi
  base="$ref"
else
  # No PR context: there is no base to scope the diff to. `ci` on a push to
  # dev/main runs this too; the full suite is the promotion's job (#1860).
  skip "no PR base to scope to (not a pull_request event with GITHUB_BASE_REF set, and PR_GO_TEST_BASE is unset)"
fi

if ! base_sha="$(git rev-parse --verify --quiet "${base}^{commit}")"; then
  echo "pr-go-test: FAIL base '${base}' does not resolve to a commit." >&2
  echo "  A declared base that cannot be resolved is a broken selection, not a" >&2
  echo "  reason to skip (#1860)." >&2
  exit 1
fi

changed="$(git diff --name-only --diff-filter=ACMRD "${base_sha}...HEAD" -- apps/server)" || {
  echo "pr-go-test: FAIL cannot diff ${base_sha}...HEAD; refusing to skip silently." >&2
  exit 1
}

if [ -z "$changed" ]; then
  skip "no apps/server file changed against ${base}"
fi

changed_go="$(printf '%s\n' "$changed" | grep -E '\.go$' || true)"

# A module manifest change can break any package and is exactly the PR whose
# tests nobody runs today: select the whole module rather than skipping.
run_whole_module=0
if printf '%s\n' "$changed" | grep -Eq '^apps/server/(go\.mod|go\.sum)$'; then
  run_whole_module=1
fi

# ---- select the touched packages -----------------------------------------
# (relative to apps/server, as `go test` wants them)
pkgs=()
add_pkg() {
  local pkg="$1"
  local existing
  if [ "${#pkgs[@]}" -gt 0 ]; then
    for existing in "${pkgs[@]}"; do
      [ "$existing" = "$pkg" ] && return 0
    done
  fi
  pkgs+=("$pkg")
}

# True when the directory is inside a module nested below apps/server (e.g.
# pkg/skillbundle): its packages belong to that module, not to `go test` run
# from apps/server, and `ci` runs them in their own step.
in_nested_module() {
  local dir="$1"
  while [ "$dir" != "$server_dir" ] && [ "$dir" != "/" ] && [ -n "$dir" ]; do
    if [ -f "$dir/go.mod" ]; then
      return 0
    fi
    dir="$(dirname "$dir")"
  done
  return 1
}

if [ "$run_whole_module" -eq 1 ]; then
  echo "pr-go-test: note: apps/server/go.mod or go.sum changed; running the whole server module (./...)"
  add_pkg "./..."
elif [ -n "$changed_go" ]; then
  while IFS= read -r dir; do
    [ -n "$dir" ] || continue
    # `git diff -- apps/server` yields repo-root-relative paths, so the module
    # prefix is exactly `apps/server`; a file in the module root maps to ".".
    rel="${dir#apps/server}"
    rel="${rel#/}"
    target="$server_dir${rel:+/$rel}"
    case "$rel" in
      tests | tests/*)
        echo "pr-go-test: note: skipping ./${rel} (DB-backed integration suite; needs Postgres, runs on the promotion)"
        continue
        ;;
    esac
    if [ ! -d "$target" ]; then
      # A deleted package (or a path that never was one).
      continue
    fi
    # A directory with no Go files at its top level is not a package (testdata,
    # migrations, a directory whose only Go files moved away).
    if ! compgen -G "$target/*.go" >/dev/null; then
      continue
    fi
    if [ "$rel" != "" ] && in_nested_module "$target"; then
      echo "pr-go-test: note: skipping ./${rel} (nested module; ci tests it separately)"
      continue
    fi
    if [ -z "$rel" ]; then
      add_pkg "."
    else
      add_pkg "./${rel}"
    fi
  done < <(printf '%s\n' "$changed_go" | while IFS= read -r file; do dirname "$file"; done | sort -u)
fi

if [ "$run_whole_module" -eq 0 ]; then
  if [ -z "$changed_go" ]; then
    # Non-Go inputs only (domain/schemas, fixtures): the pinned cross-cutting
    # tests read those files, so running them is the scoped answer.
    echo "pr-go-test: note: no Go file changed under apps/server; running the pinned cross-cutting packages, whose tests read those inputs"
  elif [ "${#pkgs[@]}" -eq 0 ]; then
    skip "no testable apps/server Go package changed against ${base}"
  fi

  for ccpkg in "${CROSS_CUTTING[@]}"; do
    if [ ! -d "$server_dir/$ccpkg" ] || ! compgen -G "$server_dir/$ccpkg/*.go" >/dev/null; then
      echo "pr-go-test: FAIL the pinned cross-cutting package apps/server/${ccpkg} is gone." >&2
      echo "  Its tests read source outside their own package (see this script's" >&2
      echo "  header); restore the package, or remove it from CROSS_CUTTING in the" >&2
      echo "  same change that removes the invariant it guards (#1860)." >&2
      exit 1
    fi
    add_pkg "./${ccpkg}"
  done
fi

if [ "${#pkgs[@]}" -eq 0 ]; then
  skip "no testable apps/server package changed against ${base}"
fi

# ---- run ------------------------------------------------------------------
cd "$server_dir"
echo "pr-go-test: the PR touches ${#pkgs[@]} apps/server package(s); running their unit tests (-short, base ${base_sha:0:12}):"
for pkg in "${pkgs[@]}"; do
  echo "  ${pkg}"
done

if ! "$go_bin" test -short -count=1 -timeout "$timeout" "${pkgs[@]}"; then
  echo "pr-go-test: FAIL a unit test in a package this PR touches fails." >&2
  echo "  This is the #1860 gap: server / Unit Tests does not run on a PR, so a" >&2
  echo "  green merge would have carried the failure to the dev -> main cut." >&2
  echo "  Fix the failure above (or the test, if the behaviour change is intended)." >&2
  exit 1
fi

echo "pr-go-test: OK (${#pkgs[@]} package(s) this PR touches pass their -short unit tests)"
