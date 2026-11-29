#!/usr/bin/env bash
# Guard: apps/server must compile and its fx dependency graph must validate.
#
# WHY (#1315). The required `ci` job on a PR to `dev` never compiled or
# constructed `apps/server`: the preflight guards are static or shell, and the
# only suite that ran `go test ./...` was the `dev -> main` promotion. So
# `18d3041e7` (#1287) merged a server with an fx dependency cycle
# (agents -> mcp -> projects -> agents), every other check stayed green, and
# `dev`'s server crash-looped (14 restarts, exit 1) for roughly an hour; the
# fix had to be hotfix-merged (#1313). An fx cycle is a *runtime* failure --
# the packages compile, `go vet` is clean, and `fx.New(...).Run()` aborts -- so
# only constructing or validating the graph catches it. #1313 added exactly
# that as `TestFxGraphValidates` (`fx.ValidateApp` over the real
# `coreFxOptions()` + `featureFxOptions(...)`: hermetic, no DB/storage/network,
# ~50 ms warm), but it lived where nothing on a `dev` PR ran it.
#
# This guard runs it from scripts/preflight/all.sh, i.e. in the required `ci`
# job, on every PR:
#
#   1. `go build ./...` -- the module must compile. Cheap on a warm cache (the
#      route-authority guard and swagger generation above this step have
#      already compiled it) and covers the cmd/* binaries the test does not.
#   2. `go test ./cmd/server -run '^TestFxGraphValidates$' -v` -- the graph
#      check itself, plus a required `--- PASS: TestFxGraphValidates` line.
#
# `go test -run` exits 0 with "no tests to run" when the name matches nothing,
# so a rename, a deletion or a `//go:build` tag that excludes the file would
# silently disarm this guard. The source is checked first and the PASS line is
# required afterwards: a guard that stops asserting must fail, not pass.
#
# Env: FX_GRAPH_GO (default `go`) -- the toolchain to invoke.
set -euo pipefail

root="$(git rev-parse --show-toplevel)"
server_dir="$root/apps/server"
test_file="$server_dir/cmd/server/fx_graph_test.go"
test_name="TestFxGraphValidates"
go_bin="${FX_GRAPH_GO:-go}"

if [ ! -d "$server_dir" ]; then
  echo "fx-graph: FAIL $server_dir does not exist; cannot validate the server graph." >&2
  exit 1
fi

if [ ! -f "$test_file" ] ||
  ! grep -Fq "func ${test_name}(t *testing.T)" "$test_file"; then
  echo "fx-graph: FAIL ${test_name} is gone from apps/server/cmd/server/fx_graph_test.go." >&2
  echo "  That test is the only check in the required 'ci' job that constructs" >&2
  echo "  apps/server's fx graph (fx.ValidateApp over coreFxOptions() +" >&2
  echo "  featureFxOptions(...)), so an fx dependency cycle would merge green and" >&2
  echo "  crash-loop 'dev' again -- the #1315 failure. Restore the test (or rename" >&2
  echo "  it and update this guard in the same change)." >&2
  exit 1
fi

cd "$server_dir"

echo "fx-graph: apps/server must compile (${go_bin} build ./...)"
if ! "$go_bin" build ./...; then
  echo "fx-graph: FAIL apps/server does not compile; the shipped server image cannot build." >&2
  exit 1
fi

out_file="$(mktemp)"
trap 'rm -f "$out_file"' EXIT

echo "fx-graph: validating the fx graph (${test_name})"
if ! "$go_bin" test ./cmd/server -run "^${test_name}$" -count=1 -v -timeout 120s \
  >"$out_file" 2>&1; then
  cat "$out_file" >&2
  echo "fx-graph: FAIL ${test_name} failed -- apps/server's fx graph does not validate," >&2
  echo "  so the server would exit 1 on startup. Fix the cycle/missing provider above." >&2
  exit 1
fi

# -run matching nothing, and a skipped test, both exit 0. Neither proves the
# graph was validated, so require the PASS line the test itself prints.
if ! pass_line="$(grep -E -- "--- PASS: ${test_name}( |$)" "$out_file" | head -n 1)"; then
  cat "$out_file" >&2
  echo "fx-graph: FAIL ${test_name} did not run or did not pass (no '--- PASS: ${test_name}')." >&2
  echo "  A renamed, build-tag-excluded or skipped test exits 0 while validating" >&2
  echo "  nothing; the graph guard would be silently disarmed (#1315)." >&2
  exit 1
fi

echo "fx-graph: ${pass_line# }"
echo "fx-graph: OK (apps/server builds and its fx graph validates)"
