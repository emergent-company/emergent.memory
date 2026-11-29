#!/usr/bin/env bash
# Guard: every raw read of kb.project_object_schema_registry in apps/server/domain
# excludes retired rows (task 2.11's lint half, #1348).
#
# WHY. Task 2.11 made every live-type read filter `superseded_at IS NULL` and
# added a source-scanning lint to keep it that way:
# TestDomainRegistryReadsCarryTheSupersededPredicate in
# apps/server/domain/schemaregistry/repository_query_lint_test.go. The lint is
# the durable half of 2.11 -- it walks every domain package, fails when it stops
# finding queries at all, and fails a stale allowlist entry -- but it lived where
# a `dev` PR could not reach it. server.yml has no `pull_request` trigger; it runs
# on workflow_call from promotion.yml (`dev -> main`) and on pushes to `main`.
# The required `ci` job on a feature PR ran `scripts/preflight/all.sh` (shell
# guards only) and the web-ui gateway's `go test -run Ratchet`, so a PR could add
# a registry read without the predicate and `ci` stayed green: the miss surfaced
# only at promotion, or after a merge to `main` -- the wrong side of the merge.
# The class of read #1257 spent a review round finding (discovery's
# RegisteredTypeNames, the MCP type lists) could be reintroduced silently, and a
# retired row would be listed as a live type until someone promoted.
#
# The test needs no database -- it reads source -- so it can run in the required
# `ci` job. This guard runs it from scripts/preflight/all.sh, which the
# `Preflight guards` step already executes, on every PR:
#
#   cd apps/server && go test ./domain/schemaregistry \
#     -run '^TestDomainRegistry' -count=1 -v
#
# The selector covers the walk *and* the detector's shape fixtures
# (TestDomainRegistryReadLintDetector), so a change that blinds the detector --
# a builder read it stops seeing, a write it misclassifies -- fails the required
# `ci` job instead of waiting for promotion. Both tests read source only; neither
# needs a database. The `--- PASS:` line required below is the walk's, so the
# guard still refuses a tree where nothing ran.
#
# `-count=1` is load-bearing. The test reads the domain tree through os.ReadFile,
# which Go's test cache does not model, so a cached PASS would survive a new
# unfiltered read added in a *different* package (the regression the lint exists
# to catch) and this guard would report green on a tree it never re-scanned.
#
# `go test -run` exits 0 with "no tests to run" when the name matches nothing, so
# a rename, a deletion or a `//go:build` tag that excludes the file would
# silently disarm this guard. The test source is checked first and the
# `--- PASS: <name>` line is required afterwards: a guard that stops asserting
# must fail, not pass.
#
# Env: REGISTRY_PREDICATE_GO (default `go`) -- the toolchain to invoke.
set -euo pipefail

root="$(git rev-parse --show-toplevel)"
server_dir="$root/apps/server"
pkg_dir="domain/schemaregistry"
test_file="$server_dir/$pkg_dir/repository_query_lint_test.go"
test_name="TestDomainRegistryReadsCarryTheSupersededPredicate"
go_bin="${REGISTRY_PREDICATE_GO:-go}"

if [ ! -d "$server_dir" ]; then
  echo "registry-read-predicate: FAIL $server_dir does not exist; cannot scan the domain tree." >&2
  exit 1
fi

if [ ! -f "$test_file" ] ||
  ! grep -Fq "func ${test_name}(t *testing.T)" "$test_file"; then
  echo "registry-read-predicate: FAIL ${test_name} is gone from apps/server/${pkg_dir}/repository_query_lint_test.go." >&2
  echo "  That test is the only check in the required 'ci' job that scans" >&2
  echo "  apps/server's domain packages for a read of kb.project_object_schema_registry" >&2
  echo "  without the live-row predicate, so an unfiltered read (a retired row" >&2
  echo "  offered as a live type) would merge green -- the #1348 gap. Restore the" >&2
  echo "  test (or rename it and update this guard in the same change)." >&2
  exit 1
fi

cd "$server_dir"

out_file="$(mktemp)"
trap 'rm -f "$out_file"' EXIT

echo "registry-read-predicate: scanning apps/server/${pkg_dir} (${test_name})"
if ! "$go_bin" test "./$pkg_dir" -run "^TestDomainRegistry" -count=1 -v -timeout 120s \
  >"$out_file" 2>&1; then
  cat "$out_file" >&2
  echo "registry-read-predicate: FAIL ${test_name} failed -- a domain query reads" >&2
  echo "  kb.project_object_schema_registry without a liveness predicate, or the" >&2
  echo "  scan itself is broken. Add 'superseded_at IS NULL' (or the deliberate" >&2
  echo "  'superseded_at IS NOT NULL' retired read) to the statement named above." >&2
  exit 1
fi

# -run matching nothing, and a skipped test, both exit 0. Neither scanned the
# domain tree, so require the PASS line the test itself prints.
if ! pass_line="$(grep -E -- "--- PASS: ${test_name}( |$)" "$out_file" | head -n 1)"; then
  cat "$out_file" >&2
  echo "registry-read-predicate: FAIL ${test_name} did not run or did not pass (no '--- PASS: ${test_name}')." >&2
  echo "  A renamed, build-tag-excluded or skipped test exits 0 while scanning" >&2
  echo "  nothing; the registry-read liveness guard would be silently disarmed" >&2
  echo "  (#1348)." >&2
  exit 1
fi

echo "registry-read-predicate: ${pass_line# }"
echo "registry-read-predicate: OK (every domain registry read carries the liveness predicate)"
